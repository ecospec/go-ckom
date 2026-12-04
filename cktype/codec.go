// Package cktype provides Go values and codecs for ClickHouse data types.
package cktype

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"reflect"
	"strconv"
)

func digit(c byte) bool { return c >= '0' && c <= '9' }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func setDecoded[T any](dst *T, v T, err error) error {
	if err == nil {
		*dst = v
	}
	return err
}

func parseInto[T any](dst *T, s string, parse func(string) (T, error)) error {
	v, err := parse(s)
	return setDecoded(dst, v, err)
}

func consumeBinary[T any](dst *T, src []byte, read func([]byte) (T, int, error)) (int, error) {
	v, n, err := read(src)
	return n, setDecoded(dst, v, err)
}

func readUint16[T ~uint16](dst *T, src []byte) (int, error) {
	if len(src) < 2 {
		return 0, io.ErrUnexpectedEOF
	}
	*dst = T(binary.LittleEndian.Uint16(src))
	return 2, nil
}

func readFixed[T any](src []byte, width int, decode func([]byte) (T, error)) (T, int, error) {
	if len(src) < width {
		var zero T
		return zero, 0, io.ErrUnexpectedEOF
	}
	out, err := decode(src)
	if err != nil {
		return out, 0, err
	}
	return out, width, nil
}

// jsonString requires a JSON string, including when called outside a JSON decoder.
func jsonString(data []byte) (string, error) {
	if jsontext.Value(data).Kind() != '"' {
		return "", fmt.Errorf("cktype: expected JSON string")
	}
	out, err := jsontext.AppendUnquote(nil, bytes.Trim(data, " \t\r\n"))
	return string(out), err
}

func jsonNumber(data []byte) bool {
	v := jsontext.Value(data)
	return len(data) != 0 && (digit(data[0]) || data[0] == '-') &&
		digit(data[len(data)-1]) && v.Kind() == '0' && v.IsValid()
}

func marshalString(s string) ([]byte, error) { return jsontext.AppendQuote(nil, s) }

func unmarshalString(data []byte, parse func(string) error) error {
	s, err := jsonString(data)
	if err != nil {
		return err
	}
	return parse(s)
}

func exactScanValue[T any](src any) (T, bool) {
	switch v := src.(type) {
	case T:
		return v, true
	case *T:
		if v != nil {
			return *v, true
		}
	}
	var zero T
	return zero, false
}

// scanWith handles SQL text, bytes and exact values without mutating on error.
func scanWith[T any](dst *T, src any, text func(string) error, raw func([]byte) error, check func(T) error) error {
	switch v := src.(type) {
	case string:
		return text(v)
	case []byte:
		if raw != nil {
			return raw(v)
		}
		return text(string(v))
	}
	if v, ok := exactScanValue[T](src); ok {
		if check != nil {
			return setDecoded(dst, v, check(v))
		}
		*dst = v
		return nil
	}
	return fmt.Errorf("cktype: cannot scan %T into %T", src, dst)
}

func scanText[T any](dst *T, src any, parse func(string) error) error {
	return scanWith(dst, src, parse, nil, nil)
}

func scanJSON[T any](dst *T, src any, parse func([]byte) error, check func(T) error) error {
	return scanWith(dst, src, func(s string) error { return parse([]byte(s)) }, parse, check)
}

func jsonSQLValue(g jsonv2.Marshaler) (driver.Value, error) {
	raw, err := g.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

func integerText(src any) (string, bool) {
	v := reflect.ValueOf(src)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), true
	}
	return "", false
}

func isJSONNull(data []byte) bool {
	return bytes.Equal(bytes.Trim(data, " \t\r\n"), []byte("null"))
}

func isNilPointer(v any) bool {
	return v == nil || (reflect.ValueOf(v).Kind() == reflect.Pointer && reflect.ValueOf(v).IsNil())
}

// unmarshalArray leaves all validation and assignment to the caller.
func unmarshalArray[T any](data []byte, dst *T) error {
	if jsontext.Value(data).Kind() != '[' {
		return fmt.Errorf("cktype: expected JSON array")
	}
	return jsonv2.Unmarshal(data, dst)
}
