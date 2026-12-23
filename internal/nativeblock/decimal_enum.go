package nativeblock

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

type ColDecimal32 struct{ decimalColumn[int32] }
type ColDecimal64 struct{ decimalColumn[int64] }
type ColDecimal128 struct{ decimalColumn[cktype.Int128] }
type ColDecimal256 struct{ decimalColumn[cktype.Int256] }

type coefficient interface {
	int32 | int64 | cktype.Int128 | cktype.Int256
}

type decimalColumn[T coefficient] struct {
	values[T]
	Precision, Scale uint8
	decl             string
}

func (c *decimalColumn[T]) maxPrecision() uint8 {
	var zero T
	switch any(zero).(type) {
	case int32:
		return 9
	case int64:
		return 18
	case cktype.Int128:
		return 38
	default:
		return 76
	}
}
func (c *decimalColumn[T]) spec() cktype.DecimalSpec {
	p := c.Precision
	if p == 0 {
		p = c.maxPrecision()
	}
	return cktype.DecimalSpec{Precision: p, Scale: c.Scale}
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
	want, _ := (cktype.DecimalSpec{Precision: c.maxPrecision()}).ByteWidth()
	if have != want {
		return 0, fmt.Errorf("nativeblock: %s requires width %d", c.Type(), want)
	}
	return have, nil
}
func appendCoefficient[T coefficient](b []byte, v T) []byte {
	switch x := any(v).(type) {
	case int32:
		return binary.LittleEndian.AppendUint32(b, uint32(x))
	case int64:
		return binary.LittleEndian.AppendUint64(b, uint64(x))
	case cktype.Int128:
		out, _ := x.AppendBinary(b)
		return out
	case cktype.Int256:
		out, _ := x.AppendBinary(b)
		return out
	default:
		panic("unreachable decimal coefficient")
	}
}
func readCoefficient[T coefficient](b []byte) T {
	var zero T
	switch any(zero).(type) {
	case int32:
		return any(int32(binary.LittleEndian.Uint32(b))).(T)
	case int64:
		return any(int64(binary.LittleEndian.Uint64(b))).(T)
	case cktype.Int128:
		v, _, _ := cktype.ReadInt128Binary(b)
		return any(v).(T)
	default:
		v, _, _ := cktype.ReadInt256Binary(b)
		return any(v).(T)
	}
}
func (c *decimalColumn[T]) DecimalAt(row int) (cktype.Decimal, error) {
	var buf [32]byte
	d, _, err := c.spec().ReadBinary(appendCoefficient(buf[:0], c.Data[row]))
	return d, err
}
func (c *decimalColumn[T]) RowAny(row int) any {
	d, err := c.DecimalAt(row)
	if err != nil {
		return nil
	}
	return d
}
func (c *decimalColumn[T]) AppendDecimal(src cktype.Decimal) error {
	if _, err := c.width(); err != nil {
		return err
	}
	return c.appendDecimal(c.spec(), src)
}
func (c *decimalColumn[T]) AppendDecimals(src []cktype.Decimal) error {
	if _, err := c.width(); err != nil {
		return err
	}
	start, spec := c.Rows(), c.spec()
	c.Data = slices.Grow(c.Data, len(src))
	for _, v := range src {
		if err := c.appendDecimal(spec, v); err != nil {
			c.truncate(start)
			return err
		}
	}
	return nil
}
func (c *decimalColumn[T]) appendDecimal(spec cktype.DecimalSpec, v cktype.Decimal) error {
	var buf [32]byte
	b, err := spec.AppendBinary(buf[:0], v)
	if err == nil {
		c.Data = append(c.Data, readCoefficient[T](b))
	}
	return err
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
	default:
		return badValue(c.Type(), v)
	}
	return nil
}

var decimalBounds = func() [77][2]cktype.Int256 {
	var bounds [77][2]cktype.Int256
	bounds[0] = [2]cktype.Int256{cktype.Int256FromInt64(-1), {1}}
	for p := 1; p < len(bounds); p++ {
		for side, previous := range bounds[p-1] {
			var carry uint64
			for i, limb := range previous {
				hi, lo := bits.Mul64(limb, 10)
				var overflow uint64
				bounds[p][side][i], overflow = bits.Add64(lo, carry, 0)
				carry = hi + overflow
			}
		}
	}
	return bounds
}()

func checkCoefficient[T coefficient](spec cktype.DecimalSpec, data []T) error {
	bound := decimalBounds[spec.Precision]
	for _, v := range data {
		var inRange bool
		switch n := any(v).(type) {
		case int32:
			inRange = int64(n) > int64(bound[0][0]) && int64(n) < int64(bound[1][0])
		case int64:
			inRange = n > int64(bound[0][0]) && n < int64(bound[1][0])
		case cktype.Int128:
			low := cktype.Int128{bound[0][0], bound[0][1]}
			high := cktype.Int128{bound[1][0], bound[1][1]}
			inRange = n.Cmp(low) > 0 && n.Cmp(high) < 0
		case cktype.Int256:
			inRange = n.Cmp(bound[0]) > 0 && n.Cmp(bound[1]) < 0
		}
		if !inRange {
			return fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", spec.Precision, spec.Scale)
		}
	}
	return nil
}
func (c *decimalColumn[T]) encode(w output) error {
	if _, err := c.width(); err != nil {
		return err
	}
	if err := checkCoefficient(c.spec(), c.Data); err != nil {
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
	if nulls == nil {
		return readFixed(&c.values, r, rows, nil)
	}
	idx := 0
	return readFixed(&c.values, r, rows, func(part []T) error {
		base := idx
		idx += len(part)
		var zero T
		for i := range part {
			if nulls[base+i] != 0 {
				part[i] = zero
			}
		}
		return nil
	})
}

type ColEnum8 struct{ enumColumn[int8] }
type ColEnum16 struct{ enumColumn[int16] }

type enumColumn[T int8 | int16] struct {
	values[T]
	members []chtype.EnumMember
	labels  map[T]string
	codes   map[string]T
}

func (c *enumColumn[T]) Type() string {
	var b strings.Builder
	var zero T
	if _, ok := any(zero).(int16); ok {
		b.WriteString("Enum16(")
	} else {
		b.WriteString("Enum8(")
	}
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
	c.members = m
	c.codes = make(map[string]T, len(m))
	c.labels = make(map[T]string, len(m))
	for _, e := range m {
		c.codes[e.Name] = T(e.Value)
		c.labels[T(e.Value)] = e.Name
	}
}
func (c *enumColumn[T]) RowAny(row int) any { return c.labels[c.Data[row]] }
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
func (c *enumColumn[T]) DecodeColumn(r *wire.Reader, rows int) error {
	return readFixed(&c.values, r, rows, c.check)
}
func (c *enumColumn[T]) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if nulls == nil {
		return c.DecodeColumn(r, rows)
	}
	idx := 0
	return readFixed(&c.values, r, rows, func(part []T) error {
		base := idx
		idx += len(part)
		for i, v := range part {
			if nulls[base+i] != 0 {
				if len(c.members) > 0 {
					part[i] = T(c.members[0].Value)
				}
				continue
			}
			if _, ok := c.labels[v]; !ok {
				return fmt.Errorf("nativeblock: unknown enum code %d", v)
			}
		}
		return nil
	})
}
