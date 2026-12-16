package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
)

// DecodeStrictJSON is DecodeJSONObject refusing every key outside allowed.
func DecodeStrictJSON(data []byte, target any, allowed ...string) (map[string]json.RawMessage, error) {
	fields, err := DecodeJSONObject(data, target)
	for key := range fields {
		if !slices.Contains(allowed, key) {
			return nil, fmt.Errorf("unknown JSON key %q", key)
		}
	}
	return fields, err
}

// DecodeJSONObject decodes one JSON object without duplicate keys and returns every key with its raw value.
func DecodeJSONObject(data []byte, target any) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if opening != json.Delim('{') {
		return nil, errors.New("JSON object required")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("invalid JSON object key")
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return nil, err
	}
	return fields, nil
}
