package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

func validateTemplateOverlayField(path string, source, supplied json.RawMessage) error {
	value, omitted, err := templateOverlayFieldValue(supplied)
	if err != nil {
		return &ValidationError{Message: path, Cause: ErrValidation}
	}
	if omitted {
		return nil
	}
	expected, _, err := templateOverlayFieldValue(source)
	if err != nil || !bytes.Equal(value, expected) {
		return &ValidationError{Message: path + " differs from the template", Cause: ErrValidation}
	}
	return nil
}

func templateOverlayFieldValue(raw json.RawMessage) ([]byte, bool, error) {
	if len(raw) == 0 {
		return nil, true, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, false, ErrValidation
	}
	encoded, err := json.Marshal(value)
	return encoded, bytes.Equal(encoded, []byte(`{}`)) || bytes.Equal(encoded, []byte(`[]`)), err
}
