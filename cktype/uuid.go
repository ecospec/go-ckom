package cktype

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"io"
	"uuid"
)

// UUID is a UUID in RFC 9562 byte order.
type UUID uuid.UUID

// NewUUID generates a random version 4 UUID.
func NewUUID() UUID { return UUID(uuid.New()) }

// NewUUIDv7 generates a version 7 UUID.
func NewUUIDv7() UUID { return UUID(uuid.NewV7()) }

// ParseUUID parses UUID text using the standard library parser.
func ParseUUID(s string) (UUID, error) {
	u, err := uuid.Parse(s)
	return UUID(u), err
}

// MustParseUUID parses s and panics if it is invalid.
func MustParseUUID(s string) UUID { return must(ParseUUID(s)) }

// UUIDFromBytes copies exactly 16 RFC-order bytes.
func UUIDFromBytes(src []byte) (UUID, error) {
	if len(src) != 16 {
		return UUID{}, fmt.Errorf("cktype: UUID requires 16 bytes, got %d", len(src))
	}
	return UUID(src), nil
}

// String returns the canonical lowercase dashed UUID.
func (u UUID) String() string { return uuid.UUID(u).String() }

// Bytes returns the RFC-order bytes by value.
func (u UUID) Bytes() [16]byte { return [16]byte(u) }

// IsZero reports whether all UUID bits are zero.
func (u UUID) IsZero() bool { return u == UUID{} }

// Compare compares two UUIDs in RFC byte order.
func (u UUID) Compare(v UUID) int { return uuid.UUID(u).Compare(uuid.UUID(v)) }

// AppendText appends the canonical UUID.
func (u UUID) AppendText(dst []byte) ([]byte, error) { return uuid.UUID(u).AppendText(dst) }

// MarshalText returns the canonical UUID.
func (u UUID) MarshalText() ([]byte, error) { return u.AppendText(nil) }

// UnmarshalText parses UUID text.
func (u *UUID) UnmarshalText(data []byte) error { return u.parse(string(data)) }

func (u *UUID) parse(s string) error {
	v, err := ParseUUID(s)
	return setDecoded(u, v, err)
}

// MarshalJSON encodes the canonical UUID as a JSON string.
func (u UUID) MarshalJSON() ([]byte, error) { return marshalString(u.String()) }

// UnmarshalJSON parses a UUID in a JSON string.
func (u *UUID) UnmarshalJSON(data []byte) error { return unmarshalString(data, u.parse) }

// Value supplies UUID text to database/sql.
func (u UUID) Value() (driver.Value, error) { return u.String(), nil }

// Scan accepts UUID values or UUID text. A []byte of length 16 carries RFC
// big-endian bytes. All other []byte inputs are parsed as UUID text.
func (u *UUID) Scan(src any) error {
	switch v := src.(type) {
	case uuid.UUID:
		*u = UUID(v)
		return nil
	case []byte:
		if len(v) == 16 {
			*u = UUID(v)
			return nil
		}
	}
	return scanText(u, src, u.parse)
}

// AppendClickHouseBinary appends the UUID in ClickHouse's two little-endian lanes.
func (u UUID) AppendClickHouseBinary(dst []byte) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, binary.BigEndian.Uint64(u[:8]))
	return binary.LittleEndian.AppendUint64(dst, binary.BigEndian.Uint64(u[8:]))
}

// ReadClickHouseBinary consumes one ClickHouse UUID field.
func (u *UUID) ReadClickHouseBinary(src []byte) (int, error) {
	v, n, err := ReadUUIDClickHouseBinary(src)
	return n, setDecoded(u, v, err)
}

// ReadUUIDClickHouseBinary reads a ClickHouse UUID into RFC byte order.
func ReadUUIDClickHouseBinary(src []byte) (UUID, int, error) {
	if len(src) < 16 {
		return UUID{}, 0, io.ErrUnexpectedEOF
	}
	var u UUID
	binary.BigEndian.PutUint64(u[:8], binary.LittleEndian.Uint64(src[:8]))
	binary.BigEndian.PutUint64(u[8:], binary.LittleEndian.Uint64(src[8:]))
	return u, 16, nil
}
