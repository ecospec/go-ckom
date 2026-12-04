package cktype

import (
	"bytes"
	"database/sql/driver"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
)

const (
	// DefaultMaxJSONDocBytes is the default object size limit, including whitespace.
	DefaultMaxJSONDocBytes = 16 << 20
	// DefaultMaxJSONDocDepth counts the root object as depth one.
	DefaultMaxJSONDocDepth = 128
)

type jsonDocOptions struct {
	size, depth int
}

// JSONDocOption configures validation of a JSON document.
type JSONDocOption func(*jsonDocOptions)

// WithMaxJSONBytes sets a positive document size limit.
func WithMaxJSONBytes(n int) JSONDocOption { return func(o *jsonDocOptions) { o.size = n } }

// WithMaxJSONDepth sets a positive container depth limit, including the root.
func WithMaxJSONDepth(n int) JSONDocOption { return func(o *jsonDocOptions) { o.depth = n } }

// JSONDoc is an immutable validated JSON object. Its zero value represents {}.
type JSONDoc struct {
	raw []byte
}

// ParseJSONDoc validates and copies exactly one JSON object. Its original
// spelling, including whitespace and numeric lexemes, is preserved.
func ParseJSONDoc(raw []byte, opts ...JSONDocOption) (JSONDoc, error) {
	cfg := jsonDocOptions{size: DefaultMaxJSONDocBytes, depth: DefaultMaxJSONDocDepth}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.size < 1 || cfg.depth < 1 {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc limits must be positive")
	}
	if len(raw) > cfg.size {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc exceeds %d bytes", cfg.size)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(false), jsontext.AllowInvalidUTF8(false))
	if dec.PeekKind() != '{' {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc requires an object")
	}
	for {
		if _, err := dec.ReadToken(); err != nil {
			return JSONDoc{}, err
		}
		if depth := dec.StackDepth(); depth > cfg.depth {
			return JSONDoc{}, fmt.Errorf("cktype: JSONDoc exceeds depth %d", cfg.depth)
		} else if depth == 0 {
			break
		}
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err != nil {
			return JSONDoc{}, err
		}
		return JSONDoc{}, fmt.Errorf("cktype: trailing JSON after document")
	}
	return JSONDoc{raw: bytes.Clone(raw)}, nil
}

// MustParseJSONDoc parses one JSON object and panics on error.
func MustParseJSONDoc(raw []byte) JSONDoc { return must(ParseJSONDoc(raw)) }

// Bytes returns an owned copy of the JSON object.
func (d JSONDoc) Bytes() []byte { return d.AppendJSON(nil) }

// AppendJSON appends the original JSON object.
func (d JSONDoc) AppendJSON(dst []byte) []byte {
	if d.IsZero() {
		return append(dst, "{}"...)
	}
	return append(dst, d.raw...)
}

// String returns the original JSON object.
func (d JSONDoc) String() string {
	if d.IsZero() {
		return "{}"
	}
	return string(d.raw)
}

// IsZero reports whether d is the zero Go value.
func (d JSONDoc) IsZero() bool { return d.raw == nil }

// Path looks up nested object keys. JSON null returns a value with ok true.
// Traversal through a missing key or non-object returns ok false.
func (d JSONDoc) Path(path ...string) (value jsontext.Value, ok bool, err error) {
	raw := jsontext.Value(d.raw)
	if d.IsZero() {
		raw = jsontext.Value("{}")
	}
	for _, key := range path {
		if raw.Kind() != '{' {
			return nil, false, nil
		}
		raw, err = jsonObjectMember(raw, key)
		if err != nil || raw == nil {
			return nil, false, err
		}
	}
	return raw.Clone(), true, nil
}

func jsonObjectMember(raw jsontext.Value, key string) (jsontext.Value, error) {
	// The immutable input has already passed validation. Read only the values
	// on the requested path.
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.ReadToken()
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		if name.String() == key {
			return dec.ReadValue()
		}
		if err := dec.SkipValue(); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// MarshalJSON returns a caller-owned JSON object.
func (d JSONDoc) MarshalJSON() ([]byte, error) { return d.Bytes(), nil }

// UnmarshalJSON validates a JSON object and makes an owned copy.
func (d *JSONDoc) UnmarshalJSON(raw []byte) error {
	out, err := ParseJSONDoc(raw)
	return setDecoded(d, out, err)
}

// MarshalText returns an owned copy of the JSON object.
func (d JSONDoc) MarshalText() ([]byte, error) { return d.Bytes(), nil }

// AppendText appends the JSON object.
func (d JSONDoc) AppendText(dst []byte) ([]byte, error) { return d.AppendJSON(dst), nil }

// UnmarshalText parses an object encoded as JSON text.
func (d *JSONDoc) UnmarshalText(raw []byte) error { return d.UnmarshalJSON(raw) }

// Value supplies JSON object text to database/sql.
func (d JSONDoc) Value() (driver.Value, error) { return d.String(), nil }

// Scan accepts a JSON object as bytes, text, or a JSONDoc.
func (d *JSONDoc) Scan(src any) error {
	if raw, ok := src.([]byte); ok {
		return d.UnmarshalJSON(raw)
	}
	return scanText(d, src, func(s string) error { return d.UnmarshalJSON([]byte(s)) })
}

// JSONAs decodes d into T with the given JSON v2 options.
func JSONAs[T any](d JSONDoc, opts ...jsonv2.Options) (T, error) {
	var out T
	raw := d.raw
	if d.IsZero() {
		raw = []byte("{}")
	}
	if err := jsonv2.Unmarshal(raw, &out, opts...); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}
