// Package cktype provides Go values and codecs for ClickHouse data types.
package cktype

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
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

// scanText handles the text and exact-type forms common to SQL codecs.
func scanText[T any](dst *T, src any, parse func(string) error) error {
	switch v := src.(type) {
	case string:
		return parse(v)
	case []byte:
		return parse(string(v))
	case T:
		*dst = v
		return nil
	case *T:
		if v != nil {
			*dst = *v
			return nil
		}
	}
	return fmt.Errorf("cktype: cannot scan %T into %T", src, dst)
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
