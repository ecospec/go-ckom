package cktype

import (
	"fmt"
	"math/big"
)

// DecimalFromUnscaledInt64 constructs a Decimal from an explicit unscaled integer
// coefficient (e.g., 12345 at scale 2 = 123.45) and validates that |unscaled| fits
// within ClickHouse Decimal(prec, scale).
func DecimalFromUnscaledInt64(unscaled int64, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	d := Decimal{i64: unscaled, scale: int32(scale), kind: decInt64}
	if err := d.validateSpecBounds(spec); err != nil {
		return Decimal{}, err
	}
	return d, nil
}

// DecimalFromUnscaledInt128 constructs a Decimal from an explicit unscaled Int128
// coefficient using the inline 2-limb representation (zero heap allocation) and
// validates that it fits within ClickHouse Decimal(prec, scale).
func DecimalFromUnscaledInt128(unscaled Int128, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	d := decimalFromInt128(unscaled, int32(scale))
	if err := d.validateSpecBounds(spec); err != nil {
		return Decimal{}, err
	}
	return d, nil
}

// DecimalFromUnscaledBigInt constructs a Decimal from an explicit unscaled *big.Int
// coefficient (owning an internal copy) and validates ClickHouse Decimal(prec, scale) bounds.
func DecimalFromUnscaledBigInt(unscaled *big.Int, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	if unscaled == nil {
		return Decimal{}, fmt.Errorf("%w: nil unscaled big.Int", ErrDecimalSyntax)
	}
	d, err := DecimalFromBigInt(unscaled, int32(scale))
	if err != nil {
		return Decimal{}, err
	}
	if err := d.validateSpecBounds(spec); err != nil {
		return Decimal{}, err
	}
	return d, nil
}

// ParseDecimalStrict parses decimal text and strictly validates that it has no
// more than scale fractional digits (never truncates) and fits within Decimal(prec, scale).
func ParseDecimalStrict(text string, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	d, err := ParseDecimal(text)
	if err != nil {
		return Decimal{}, err
	}
	if d.scale > int32(scale) {
		return Decimal{}, fmt.Errorf("%w: %q has %d fractional digits, exceeds Decimal(%d,%d)", ErrDecimalInexact, text, d.scale, prec, scale)
	}
	rescaled, err := d.Quantize(int32(scale), RoundExact)
	if err != nil {
		return Decimal{}, err
	}
	if err := rescaled.validateSpecBounds(spec); err != nil {
		return Decimal{}, err
	}
	return rescaled, nil
}

// MustDecimalStrict parses decimal text via ParseDecimalStrict and panics on error.
func MustDecimalStrict(text string, prec, scale uint8) Decimal {
	return must(ParseDecimalStrict(text, prec, scale))
}

func (d Decimal) validateSpecBounds(spec DecimalSpec) error {
	var buf [32]byte
	if _, err := spec.AppendBinary(buf[:0], d); err != nil {
		return err
	}
	return nil
}

func decimalFromInt128(v Int128, scale int32) Decimal {
	neg := v.Sign() < 0
	var mag [2]uint64
	if neg {
		lo := ^v[0] + 1
		hi := ^v[1]
		if lo == 0 {
			hi++
		}
		mag = [2]uint64{lo, hi}
	} else {
		mag = [2]uint64{v[0], v[1]}
	}
	return decimalMagnitude(mag[1], mag[0], neg, scale)
}
