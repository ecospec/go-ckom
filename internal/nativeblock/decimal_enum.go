package nativeblock

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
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
func (c *decimalColumn[T]) RowAny(row int) any {
	var buf [32]byte
	d, _, err := c.spec().ReadBinary(appendCoefficient(buf[:0], c.Data[row]))
	if err != nil {
		return nil
	}
	return d
}
func (c *decimalColumn[T]) AppendAny(v any) error {
	if _, err := c.width(); err != nil {
		return err
	}
	var buf [32]byte
	switch x := v.(type) {
	case cktype.Decimal:
		b, err := c.spec().AppendBinary(buf[:0], x)
		if err != nil {
			return err
		}
		c.Data = append(c.Data, readCoefficient[T](b))
	case T:
		if _, _, err := c.spec().ReadBinary(appendCoefficient(buf[:0], x)); err != nil {
			return err
		}
		c.Data = append(c.Data, x)
	default:
		return badValue(c.Type(), v)
	}
	return nil
}
func (c *decimalColumn[T]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *decimalColumn[T]) encode(w output) error {
	if _, err := c.width(); err != nil {
		return err
	}
	spec := c.spec()
	return encodeValues(w, c.Data, func(w output, v T) error {
		var buf [32]byte
		b := appendCoefficient(buf[:0], v)
		if _, _, err := spec.ReadBinary(b); err != nil {
			return err
		}
		return w.raw(b)
	})
}
func (c *decimalColumn[T]) DecodeColumn(r *wire.Reader, rows int) error {
	n, err := c.width()
	if err != nil {
		return err
	}
	spec := c.spec()
	return decodeValues(&c.values, r, rows, func(r *wire.Reader) (T, error) {
		var zero T
		b, err := r.ReadRaw(n)
		if err != nil {
			return zero, err
		}
		if _, _, err := spec.ReadBinary(b); err != nil {
			return zero, err
		}
		return readCoefficient[T](b), nil
	})
}

type ColEnum8 struct{ enumColumn[int8, int8Codec] }
type ColEnum16 struct{ enumColumn[int16, int16Codec] }

type enumColumn[T int8 | int16, C scalarCodec[T]] struct {
	values[T]
	members []chtype.EnumMember
	labels  map[T]string
	codes   map[string]T
}

func (c *enumColumn[T, C]) Type() string {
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
		fmt.Fprintf(&b, "%s = %d", quoteType(m.Name), m.Value)
	}
	b.WriteByte(')')
	return b.String()
}
func (c *enumColumn[T, C]) setMembers(m []chtype.EnumMember) {
	c.members = m
	c.codes = make(map[string]T, len(m))
	c.labels = make(map[T]string, len(m))
	for _, e := range m {
		c.codes[e.Name] = T(e.Value)
		c.labels[T(e.Value)] = e.Name
	}
}
func (c *enumColumn[T, C]) RowAny(row int) any { return c.labels[c.Data[row]] }
func (c *enumColumn[T, C]) appendDefault() error {
	if len(c.members) == 0 {
		return fmt.Errorf("nativeblock: enum has no members")
	}
	return c.AppendAny(T(c.members[0].Value))
}
func (c *enumColumn[T, C]) AppendAny(v any) error {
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
func (c *enumColumn[T, C]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *enumColumn[T, C]) encode(w output) error {
	var codec C
	return encodeValues(w, c.Data, func(w output, v T) error {
		if _, ok := c.labels[v]; !ok {
			return fmt.Errorf("nativeblock: unknown enum code %d", v)
		}
		return codec.write(w, v)
	})
}
func (c *enumColumn[T, C]) DecodeColumn(r *wire.Reader, rows int) error {
	var codec C
	return decodeValues(&c.values, r, rows, func(r *wire.Reader) (T, error) {
		v, err := codec.read(r)
		if err != nil {
			return 0, err
		}
		if _, ok := c.labels[v]; !ok {
			return 0, fmt.Errorf("nativeblock: unknown enum code %d", v)
		}
		return v, nil
	})
}
