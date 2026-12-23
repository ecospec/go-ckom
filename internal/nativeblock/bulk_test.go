package nativeblock

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/wire"
)

func TestBulkFixedWireOrder(t *testing.T) {
	uuid := cktype.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	wide := cktype.UInt128{0x0807060504030201, 0x100f0e0d0c0b0a09}
	for _, tt := range []struct {
		col, decoded Column
		row          any
		wire         []byte
	}{
		{&ColUUID{}, &ColUUID{}, uuid, []byte{8, 7, 6, 5, 4, 3, 2, 1, 16, 15, 14, 13, 12, 11, 10, 9}},
		{&ColUInt128{}, &ColUInt128{}, wide, uuid[:]},
	} {
		for range 3 {
			if err := tt.col.AppendAny(tt.row); err != nil {
				t.Fatal(err)
			}
		}
		w := wire.NewWriter(nil)
		if err := writeColumn(output{Writer: w}, tt.col); err != nil {
			t.Fatal(err)
		}
		if want := bytes.Repeat(tt.wire, 3); !bytes.Equal(w.Bytes(), want) {
			t.Fatalf("%s wire = %x, want %x", tt.col.Type(), w.Bytes(), want)
		}
		if err := tt.decoded.DecodeColumn(wire.NewReader(bytes.NewReader(w.Bytes())), 3); err != nil {
			t.Fatal(err)
		}
		if got := tt.decoded.RowAny(2); got != tt.row {
			t.Fatalf("row = %v, want %v", got, tt.row)
		}
	}
}

func TestBulkStringOwnershipAndLimits(t *testing.T) {
	w := wire.NewWriter(nil)
	w.WriteString("one")
	w.WriteString("")
	w.WriteString("three")
	c := new(ColString)
	r := wire.NewReader(bytes.NewReader(w.Bytes()))
	if err := c.DecodeColumn(r, 3); err != nil {
		t.Fatal(err)
	}
	if want := []string{"one", "", "three"}; !slices.Equal(c.Values(), want) {
		t.Fatalf("values = %q, want %q", c.Values(), want)
	}
	first := c.At(0)
	r.Reset(bytes.NewReader(wire.AppendString(nil, "another value")))
	if err := c.DecodeColumn(r, 1); err != nil || first != "one" {
		t.Fatalf("redecode = %v, first = %q", err, first)
	}
	r = wire.NewReader(bytes.NewReader(w.Bytes()), wire.WithMaxStringLen(2))
	if err := c.DecodeColumn(r, 1); !errors.Is(err, wire.ErrSizeLimitExceeded) {
		t.Fatalf("string limit = %v", err)
	}
}

func TestBulkTypedColumnAppends(t *testing.T) {
	a := &ColArray{Values: new(ColUInt8)}
	input := [][]byte{{1, 2}, nil, {255}}
	if err := a.AppendByteSlices(input); err != nil {
		t.Fatal(err)
	}
	input[0][0] = 3
	offsets, flat, ok := a.ByteValues()
	if !ok || !slices.Equal(offsets, []uint64{2, 2, 3}) || !slices.Equal(flat, []byte{1, 2, 255}) {
		t.Fatalf("offsets = %v, bytes = %v", offsets, flat)
	}

	d := &ColDecimal32{Precision: 9, Scale: 2}
	one := cktype.MustParseDecimal("1.00")
	if err := d.AppendDecimal(one); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendDecimals([]cktype.Decimal{one, cktype.MustParseDecimal("1.001")}); err == nil || d.Rows() != 1 {
		t.Fatalf("inexact append = %v, rows = %d", err, d.Rows())
	}

	times := new(ColDateTime)
	if err := times.AppendTimes([]time.Time{time.Unix(0, 0), time.Unix(-1, 0)}); err == nil || times.Rows() != 0 {
		t.Fatalf("out-of-range append = %v, rows = %d", err, times.Rows())
	}
}

func TestDecimalBoundsMatchWirePrecision(t *testing.T) {
	for precision := uint8(1); precision <= 76; precision++ {
		spec := cktype.DecimalSpec{Precision: precision}
		width, _ := spec.ByteWidth()
		bounds := decimalBounds[precision]
		for _, bound := range bounds {
			for _, limb := range []cktype.Int256{bound, {bound[0] - 1, bound[1], bound[2], bound[3]}, {bound[0] + 1, bound[1], bound[2], bound[3]}} {
				raw, _ := limb.AppendBinary(nil)
				val, _, err := spec.ReadBinary(raw[:width])
				if err != nil {
					t.Fatalf("precision %d ReadBinary(%s) unexpected error: %v", precision, limb, err)
				}
				_, want := spec.AppendBinary(nil, val)
				var got error
				switch width {
				case 4:
					got = checkCoefficient(spec, []int32{readCoefficient[int32](raw)})
				case 8:
					got = checkCoefficient(spec, []int64{readCoefficient[int64](raw)})
				case 16:
					got = checkCoefficient(spec, []cktype.Int128{readCoefficient[cktype.Int128](raw)})
				default:
					got = checkCoefficient(spec, []cktype.Int256{limb})
				}
				if (got == nil) != (want == nil) {
					t.Fatalf("precision %d value %s = %v, want %v", precision, limb, got, want)
				}
			}
		}
	}
}
