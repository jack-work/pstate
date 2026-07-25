package pstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Value is an immutable, canonical JSON value. Its zero value is JSON null.
type Value struct {
	raw string
}

// ParseValue validates data and returns its deterministic compact encoding.
func ParseValue(data []byte) (Value, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return Value{}, fmt.Errorf("decode JSON value: %w", err)
	}
	if err := ensureEOF(decoder); err != nil {
		return Value{}, err
	}
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return Value{}, fmt.Errorf("encode JSON value: %w", err)
	}
	return Value{raw: string(canonical)}, nil
}

// EncodeValue converts v to an immutable JSON value.
func EncodeValue(v any) (Value, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return Value{}, fmt.Errorf("encode JSON value: %w", err)
	}
	return ParseValue(data)
}

// MustValue is ParseValue for constants and tests. It panics on invalid JSON.
func MustValue(text string) Value {
	value, err := ParseValue([]byte(text))
	if err != nil {
		panic(err)
	}
	return value
}

// Raw returns a copy of the canonical JSON encoding.
func (v Value) Raw() []byte {
	if v.raw == "" {
		return []byte("null")
	}
	return []byte(v.raw)
}

// String returns the canonical JSON encoding.
func (v Value) String() string {
	if v.raw == "" {
		return "null"
	}
	return v.raw
}

// Equal reports JSON equality. Values are canonical, so this is constant time
// apart from comparing their encodings.
func (v Value) Equal(other Value) bool { return v.String() == other.String() }

// Decode unmarshals the value into dst.
func (v Value) Decode(dst any) error {
	if err := json.Unmarshal(v.Raw(), dst); err != nil {
		return fmt.Errorf("decode stored value: %w", err)
	}
	return nil
}

// MarshalJSON implements json.Marshaler.
func (v Value) MarshalJSON() ([]byte, error) { return v.Raw(), nil }

// UnmarshalJSON implements json.Unmarshaler.
func (v *Value) UnmarshalJSON(data []byte) error {
	parsed, err := ParseValue(data)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}

func (v Value) interfaceValue() (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(v.Raw()))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func ensureEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("decode JSON value: multiple values")
	}
	return fmt.Errorf("decode JSON value: trailing data: %w", err)
}
